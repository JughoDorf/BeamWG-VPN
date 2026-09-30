// Package daemon is the BeamWG service: it owns the persistent state, runs
// one engine per network and serves the local control API used by the UI
// and the command line tool.
package daemon

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jughodorf/beamwg-vpn/internal/engine"
	"github.com/jughodorf/beamwg-vpn/internal/invite"
	"github.com/jughodorf/beamwg-vpn/internal/logring"
	"github.com/jughodorf/beamwg-vpn/internal/netconf"
	"github.com/jughodorf/beamwg-vpn/internal/platform"
	"github.com/jughodorf/beamwg-vpn/internal/signal"
	"github.com/jughodorf/beamwg-vpn/internal/version"
)

// Settings are the global preferences.
type Settings struct {
	// Profile is the name of this computer shown to other members.
	Profile string `json:"profile"`
	// GameMode gives the virtual adapters the lowest metric so that LAN
	// game broadcasts go through the virtual network (Windows).
	GameMode bool `json:"game_mode"`
	// PrivateProfile marks the virtual networks as Private (Windows).
	PrivateProfile bool `json:"private_profile"`
	// Signal is the rendezvous service for new networks.
	Signal string `json:"signal,omitempty"`
	// STUN servers (host:port); empty means the built-in list.
	STUN []string `json:"stun,omitempty"`
	// KeepRunning keeps the networks connected when the UI exits.
	KeepRunning bool `json:"keep_running"`
}

type persisted struct {
	Version  int                    `json:"version"`
	Settings Settings               `json:"settings"`
	Networks []engine.NetworkConfig `json:"networks"`
	// Suspended is set when the user closed the application: the networks
	// stay down (also after a reboot) until the application is opened.
	Suspended bool `json:"suspended,omitempty"`
}

// Daemon is the running service.
type Daemon struct {
	dir  string
	logs *logring.Ring
	logf func(string, ...any)

	mu        sync.Mutex
	st        persisted
	engines   map[string]*engine.Engine
	suspended bool

	profile atomic.Pointer[string]
	events  *broker

	dirtyMu sync.Mutex
	dirty   map[string]bool
	flushAt *time.Timer

	// Hooks for tests.
	engineOpts func(*engine.Options)
}

// DefaultStateDir is where the state file lives.
func DefaultStateDir() string {
	if runtime.GOOS == "windows" {
		pd := os.Getenv("ProgramData")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		return filepath.Join(pd, "BeamWG")
	}
	if os.Geteuid() != 0 {
		if d, err := os.UserConfigDir(); err == nil {
			return filepath.Join(d, "beamwg")
		}
	}
	return "/var/lib/beamwg"
}

func defaultProfile() string {
	if n := os.Getenv("COMPUTERNAME"); n != "" {
		return n
	}
	if n, err := os.Hostname(); err == nil && n != "" {
		if i := strings.IndexByte(n, '.'); i > 0 {
			n = n[:i]
		}
		return n
	}
	return "BeamWG"
}

// New loads (or initialises) the state in dir.
func New(dir string, logs *logring.Ring) (*Daemon, error) {
	if err := secureDir(dir); err != nil {
		return nil, fmt.Errorf("state directory %s: %w", dir, err)
	}
	d := &Daemon{
		dir:     dir,
		logs:    logs,
		logf:    logs.Logf,
		engines: map[string]*engine.Engine{},
		events:  newBroker(),
		dirty:   map[string]bool{},
	}
	b, err := os.ReadFile(d.statePath())
	switch {
	case err == nil:
		if err := json.Unmarshal(b, &d.st); err != nil {
			return nil, fmt.Errorf("corrupt state file %s: %w", d.statePath(), err)
		}
	case errors.Is(err, os.ErrNotExist):
		d.st = persisted{Version: 1, Settings: Settings{
			Profile:        defaultProfile(),
			GameMode:       true,
			PrivateProfile: true,
		}}
		if err := d.saveLocked(); err != nil {
			return nil, err
		}
	default:
		return nil, err
	}
	if d.st.Settings.Profile == "" {
		d.st.Settings.Profile = defaultProfile()
	}
	p := d.st.Settings.Profile
	d.profile.Store(&p)
	d.suspended = d.st.Suspended
	return d, nil
}

func (d *Daemon) statePath() string { return filepath.Join(d.dir, "state.json") }

// saveLocked writes the state atomically; d.mu must be held.
func (d *Daemon) saveLocked() error {
	b, err := json.MarshalIndent(d.st, "", "  ")
	if err != nil {
		return err
	}
	tmp := d.statePath() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, d.statePath())
}

func (d *Daemon) save() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := d.saveLocked(); err != nil {
		d.logf("save state: %v", err)
	}
}

func (d *Daemon) profileName() string { return *d.profile.Load() }

// Start connects the enabled networks.
func (d *Daemon) Start() {
	d.logf("BeamWG %s service starting (%s/%s), state in %s", version.Version, runtime.GOOS, runtime.GOARCH, d.dir)
	if !platform.Supported() {
		d.logf("virtual adapters are not supported on %s: networks cannot be connected", runtime.GOOS)
	}
	d.mu.Lock()
	if d.suspended {
		d.mu.Unlock()
		d.logf("networks are paused because BeamWG was closed; they reconnect when it is opened again")
		return
	}
	var ids []string
	for _, n := range d.st.Networks {
		if n.Enabled {
			ids = append(ids, n.ID)
		}
	}
	d.mu.Unlock()
	for _, id := range ids {
		if err := d.startNetwork(id); err != nil {
			d.logf("network %s: %v", id, err)
		}
	}
}

// Shutdown disconnects every network (releasing router port mappings and
// removing the adapters).
func (d *Daemon) Shutdown() {
	d.mu.Lock()
	engines := make([]*engine.Engine, 0, len(d.engines))
	for id, e := range d.engines {
		engines = append(engines, e)
		delete(d.engines, id)
	}
	d.mu.Unlock()
	var wg sync.WaitGroup
	for _, e := range engines {
		wg.Add(1)
		go func(e *engine.Engine) {
			defer wg.Done()
			e.Stop()
		}(e)
	}
	wg.Wait()
	d.logf("all networks stopped")
}

// Suspend stops the networks without disabling them (used when the UI
// exits and KeepRunning is off).
func (d *Daemon) Suspend() {
	d.setSuspended(true)
	d.Shutdown()
	d.events.publish("state", nil)
}

// Resume restarts the enabled networks after Suspend.
func (d *Daemon) Resume() {
	if d.setSuspended(false) {
		d.Start()
	}
	d.events.publish("state", nil)
}

// setSuspended persists the flag and reports whether it changed.
func (d *Daemon) setSuspended(on bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.suspended == on {
		return false
	}
	d.suspended, d.st.Suspended = on, on
	if err := d.saveLocked(); err != nil {
		d.logf("save state: %v", err)
	}
	return true
}

func (d *Daemon) networkIndexLocked(id string) int {
	return slices.IndexFunc(d.st.Networks, func(n engine.NetworkConfig) bool { return n.ID == id })
}

func (d *Daemon) options() engine.Options {
	d.mu.Lock()
	s := d.st.Settings
	d.mu.Unlock()
	opts := engine.Options{
		Profile:        d.profileName,
		Version:        version.Version,
		STUNServers:    s.STUN,
		GameMode:       s.GameMode,
		PrivateProfile: s.PrivateProfile,
		Logf:           d.logf,
		HTTPClient:     &http.Client{},
		Save:           d.onSave,
		Notify:         d.onEvent,
		CheckPrefix:    d.checkPrefix,
		Debug:          os.Getenv("BEAMWG_DEBUG") != "",
	}
	if d.engineOpts != nil {
		d.engineOpts(&opts)
	}
	return opts
}

func (d *Daemon) onSave(cfg engine.NetworkConfig) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if i := d.networkIndexLocked(cfg.ID); i >= 0 {
		d.st.Networks[i] = cfg
		if err := d.saveLocked(); err != nil {
			d.logf("save state: %v", err)
		}
	}
}

func (d *Daemon) onEvent(ev engine.Event) {
	switch ev.Type {
	case engine.EventStatus, engine.EventPresence, engine.EventJoined:
		d.markDirty(ev.Network)
	default:
		d.events.publish(ev.Type, ev)
	}
}

// markDirty coalesces status updates into one event per network every
// 250 ms.
func (d *Daemon) markDirty(id string) {
	d.dirtyMu.Lock()
	defer d.dirtyMu.Unlock()
	d.dirty[id] = true
	if d.flushAt == nil {
		d.flushAt = time.AfterFunc(250*time.Millisecond, d.flushDirty)
	}
}

func (d *Daemon) flushDirty() {
	d.dirtyMu.Lock()
	ids := d.dirty
	d.dirty = map[string]bool{}
	d.flushAt = nil
	d.dirtyMu.Unlock()
	for id := range ids {
		if st, err := d.NetworkStatus(id); err == nil {
			d.events.publish("network", st)
		}
	}
}

// checkPrefix rejects subnets overlapping another network or a LAN.
func (d *Daemon) checkPrefix(id string, p netip.Prefix) error {
	d.mu.Lock()
	for _, n := range d.st.Networks {
		if n.ID != id && n.Prefix.IsValid() && n.Prefix.Overlaps(p) {
			d.mu.Unlock()
			return fmt.Errorf("подсеть %s пересекается с сетью «%s» (%s) — сначала отключите или удалите её", p, n.Name, n.Prefix)
		}
	}
	d.mu.Unlock()
	if lan := localPrefixes(); netconf.Overlaps(p, lan) {
		return fmt.Errorf("подсеть %s пересекается с одной из локальных сетей этого компьютера", p)
	}
	return nil
}

// localPrefixes lists the subnets of the host's interfaces, excluding
// BeamWG adapters.
func localPrefixes() []netip.Prefix {
	ifaces, _ := net.Interfaces()
	var out []netip.Prefix
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 ||
			strings.HasPrefix(ifc.Name, "bwg-") || strings.HasPrefix(ifc.Name, "BeamWG") {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok {
				if ip, ok := netip.AddrFromSlice(ipn.IP); ok && ip.Unmap().Is4() {
					ones, _ := ipn.Mask.Size()
					out = append(out, netip.PrefixFrom(ip.Unmap(), ones).Masked())
				}
			}
		}
	}
	return out
}

func (d *Daemon) engine(id string) *engine.Engine {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.engines[id]
}

// startNetwork starts the engine of a stored network.
func (d *Daemon) startNetwork(id string) error {
	d.mu.Lock()
	if _, running := d.engines[id]; running {
		d.mu.Unlock()
		return nil
	}
	i := d.networkIndexLocked(id)
	if i < 0 {
		d.mu.Unlock()
		return errors.New("сеть не найдена")
	}
	cfg := d.st.Networks[i].Clone()
	d.mu.Unlock()
	e := engine.New(cfg, d.options())
	if err := e.Start(); err != nil {
		return err
	}
	d.mu.Lock()
	d.engines[id] = e
	d.mu.Unlock()
	d.markDirty(id)
	return nil
}

func (d *Daemon) stopNetwork(id string) {
	d.mu.Lock()
	e := d.engines[id]
	delete(d.engines, id)
	d.mu.Unlock()
	if e != nil {
		e.Stop()
	}
}

func (d *Daemon) setEnabled(id string, on bool) {
	d.mu.Lock()
	if i := d.networkIndexLocked(id); i >= 0 {
		d.st.Networks[i].Enabled = on
		d.saveLocked()
	}
	d.mu.Unlock()
}

// Connect enables and starts a network.
func (d *Daemon) Connect(id string) error {
	d.setEnabled(id, true)
	return d.startNetwork(id)
}

// Disconnect stops a network and keeps it disabled.
func (d *Daemon) Disconnect(id string) {
	d.setEnabled(id, false)
	d.stopNetwork(id)
	d.markDirty(id)
}

// pickPort returns a free UDP port for a new hub.
func pickPort() uint16 {
	for i := 0; i < 50; i++ {
		p := uint16(20000 + rand.IntN(40000))
		c, err := net.ListenUDP("udp4", &net.UDPAddr{Port: int(p)})
		if err == nil {
			c.Close()
			return p
		}
	}
	return 0
}

// CreateNetwork creates a new network owned by this computer.
func (d *Daemon) CreateNetwork(name, subnet string, port int) (engine.Status, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return engine.Status{}, errors.New("укажите название сети")
	}
	if len([]rune(name)) > 48 {
		return engine.Status{}, errors.New("название сети слишком длинное")
	}
	d.mu.Lock()
	var taken []netip.Prefix
	for _, n := range d.st.Networks {
		if n.Prefix.IsValid() {
			taken = append(taken, n.Prefix)
		}
	}
	sig := d.st.Settings.Signal
	d.mu.Unlock()
	taken = append(taken, localPrefixes()...)
	var prefix netip.Prefix
	var err error
	if subnet != "" {
		prefix, err = netip.ParsePrefix(strings.TrimSpace(subnet))
		if err != nil {
			return engine.Status{}, fmt.Errorf("неверная подсеть: %w", err)
		}
		if err := netconf.ValidateSubnet(prefix); err != nil {
			return engine.Status{}, err
		}
		if err := d.checkPrefix("", prefix); err != nil {
			return engine.Status{}, err
		}
	} else if prefix, err = netconf.RandomSubnet(taken); err != nil {
		return engine.Status{}, err
	}
	if port < 0 || port > 65535 {
		return engine.Status{}, errors.New("неверный порт")
	}
	if port == 0 {
		port = int(pickPort())
	}
	cfg := engine.NewHubConfig(name, prefix, uint16(port))
	if sig != "" && sig != signal.DefaultURL {
		cfg.Signal = sig
	}
	d.mu.Lock()
	d.st.Networks = append(d.st.Networks, cfg)
	err = d.saveLocked()
	d.mu.Unlock()
	if err != nil {
		return engine.Status{}, err
	}
	d.logf("network %q (%s) created: %s, port %d", name, cfg.ID, prefix, port)
	if err := d.startNetwork(cfg.ID); err != nil {
		return engine.Status{}, err
	}
	return d.NetworkStatus(cfg.ID)
}

// Join adds a network from an invitation link and starts joining it.
func (d *Daemon) Join(link string) (string, error) {
	inv, err := invite.Parse(link)
	if err != nil {
		return "", err
	}
	d.mu.Lock()
	if i := d.networkIndexLocked(inv.NetworkID); i >= 0 {
		n := d.st.Networks[i]
		d.mu.Unlock()
		if n.Role == engine.RoleHub {
			return "", errors.New("это ваша собственная сеть")
		}
		return n.ID, d.Connect(n.ID)
	}
	cfg := engine.NewMemberConfig(inv)
	d.st.Networks = append(d.st.Networks, cfg)
	err = d.saveLocked()
	d.mu.Unlock()
	if err != nil {
		return "", err
	}
	d.logf("joining network %q (%s)", cfg.Name, cfg.ID)
	return cfg.ID, d.startNetwork(cfg.ID)
}

// Remove deletes a network: the owner deletes it for good, a member
// leaves it.
func (d *Daemon) Remove(id string) error {
	if e := d.engine(id); e != nil {
		e.Leave()
	}
	d.stopNetwork(id)
	d.mu.Lock()
	i := d.networkIndexLocked(id)
	if i < 0 {
		d.mu.Unlock()
		return errors.New("сеть не найдена")
	}
	name := d.st.Networks[i].Name
	d.st.Networks = slices.Delete(d.st.Networks, i, i+1)
	err := d.saveLocked()
	d.mu.Unlock()
	d.logf("network %q removed", name)
	d.events.publish("removed", map[string]string{"id": id})
	return err
}

// NetworkStatus returns the status of one network (running or not).
func (d *Daemon) NetworkStatus(id string) (engine.Status, error) {
	if e := d.engine(id); e != nil {
		return e.Status(), nil
	}
	d.mu.Lock()
	i := d.networkIndexLocked(id)
	if i < 0 {
		d.mu.Unlock()
		return engine.Status{}, errors.New("сеть не найдена")
	}
	cfg := d.st.Networks[i].Clone()
	d.mu.Unlock()
	return engine.New(cfg, engine.Options{Profile: d.profileName}).Status(), nil
}

// StateView is returned by GET /api/state.
type StateView struct {
	Version   string          `json:"version"`
	OS        string          `json:"os"`
	Supported bool            `json:"supported"`
	Suspended bool            `json:"suspended"`
	Settings  Settings        `json:"settings"`
	Networks  []engine.Status `json:"networks"`
}

// State returns the full state for the UI.
func (d *Daemon) State() StateView {
	d.mu.Lock()
	ids := make([]string, 0, len(d.st.Networks))
	for _, n := range d.st.Networks {
		ids = append(ids, n.ID)
	}
	v := StateView{Version: version.Version, OS: runtime.GOOS, Supported: platform.Supported(),
		Suspended: d.suspended, Settings: d.st.Settings}
	d.mu.Unlock()
	for _, id := range ids {
		if st, err := d.NetworkStatus(id); err == nil {
			v.Networks = append(v.Networks, st)
		}
	}
	return v
}

// UpdateSettings changes global settings.
func (d *Daemon) UpdateSettings(s SettingsPatch) (Settings, error) {
	d.mu.Lock()
	cur := &d.st.Settings
	profileChanged := false
	if s.Profile != nil {
		p := strings.TrimSpace(*s.Profile)
		if p == "" || len([]rune(p)) > 48 {
			d.mu.Unlock()
			return Settings{}, errors.New("имя компьютера должно содержать от 1 до 48 символов")
		}
		profileChanged = p != cur.Profile
		cur.Profile = p
		d.profile.Store(&p)
	}
	if s.GameMode != nil {
		cur.GameMode = *s.GameMode
	}
	if s.PrivateProfile != nil {
		cur.PrivateProfile = *s.PrivateProfile
	}
	if s.KeepRunning != nil {
		cur.KeepRunning = *s.KeepRunning
	}
	if s.Signal != nil {
		v := strings.TrimSpace(*s.Signal)
		if v != "" {
			if _, err := signal.New(v, nil); err != nil {
				d.mu.Unlock()
				return Settings{}, err
			}
		}
		cur.Signal = v
	}
	if s.STUN != nil {
		var list []string
		for _, x := range *s.STUN {
			x = strings.TrimSpace(x)
			if x == "" {
				continue
			}
			if _, _, err := net.SplitHostPort(x); err != nil {
				d.mu.Unlock()
				return Settings{}, fmt.Errorf("STUN-сервер %q: ожидается host:port", x)
			}
			list = append(list, x)
		}
		cur.STUN = list
	}
	out := *cur
	err := d.saveLocked()
	engines := make([]*engine.Engine, 0, len(d.engines))
	for _, e := range d.engines {
		engines = append(engines, e)
	}
	d.mu.Unlock()
	if profileChanged {
		for _, e := range engines {
			e.ProfileChanged()
		}
	}
	d.events.publish("state", nil)
	return out, err
}

// SettingsPatch carries optional changes to Settings.
type SettingsPatch struct {
	Profile        *string   `json:"profile,omitempty"`
	GameMode       *bool     `json:"game_mode,omitempty"`
	PrivateProfile *bool     `json:"private_profile,omitempty"`
	Signal         *string   `json:"signal,omitempty"`
	STUN           *[]string `json:"stun,omitempty"`
	KeepRunning    *bool     `json:"keep_running,omitempty"`
}

// ApplyNetworkSettings changes a network's settings.
func (d *Daemon) ApplyNetworkSettings(id string, s engine.Settings) error {
	if e := d.engine(id); e != nil {
		return e.Apply(s)
	}
	d.mu.Lock()
	i := d.networkIndexLocked(id)
	if i < 0 {
		d.mu.Unlock()
		return errors.New("сеть не найдена")
	}
	cfg := d.st.Networks[i].Clone()
	d.mu.Unlock()
	opts := engine.Options{Profile: d.profileName, Save: d.onSave}
	if err := engine.New(cfg, opts).Apply(s); err != nil {
		return err
	}
	d.markDirty(id)
	return nil
}
