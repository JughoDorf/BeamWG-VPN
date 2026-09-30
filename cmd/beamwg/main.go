// Command beamwg is the BeamWG VPN application: the graphical client, the
// background service and a command line interface in one executable.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/jughodorf/beamwg-vpn/internal/api"
	"github.com/jughodorf/beamwg-vpn/internal/daemon"
	"github.com/jughodorf/beamwg-vpn/internal/engine"
	"github.com/jughodorf/beamwg-vpn/internal/logring"
	sigsrv "github.com/jughodorf/beamwg-vpn/internal/signal"
	"github.com/jughodorf/beamwg-vpn/internal/stun"
	"github.com/jughodorf/beamwg-vpn/internal/ui"
	"github.com/jughodorf/beamwg-vpn/internal/version"
)

const usage = `BeamWG %s — виртуальные локальные сети на AmneziaWG

Использование:
  beamwg                          запустить графический интерфейс
  beamwg "beamwg://join?..."      открыть ссылку-приглашение в интерфейсе
  beamwg ui [--no-browser]        графический интерфейс

Служба:
  beamwg daemon [--state DIR] [--socket PATH]   запустить службу в консоли
  beamwg service run|install|uninstall|start|stop   (Windows)
  beamwg driver install|uninstall                   (Windows, Wintun)

Сети (нужна запущенная служба):
  beamwg status [--json]                  состояние всех сетей
  beamwg create <имя> [--subnet 10.144.5.0/24] [--port N]
  beamwg join <ссылка>                    присоединиться по приглашению
  beamwg invite <сеть>                    ссылка для других ПК
  beamwg phone add <сеть> <имя> [--png=FILE] [--conf=FILE]
  beamwg phone show <сеть> <ключ|IP>      QR-код существующего телефона
  beamwg up|down <сеть>                   подключить / отключить
  beamwg leave <сеть>                     покинуть (или удалить свою) сеть
  beamwg kick <сеть> <ключ|IP> [--ban]    удалить участника (владелец)
  beamwg approve|reject <сеть> <ключ>     решение по заявке на вход
  beamwg set <сеть> key=value...          relay, approval, endpoint, upnp, name
  beamwg profile <имя>                    имя этого компьютера
  beamwg config [key=value...]            stun=host:port,... signal=URL gamemode=on keep_running=on
  beamwg chat <сеть> [текст]              отправить сообщение / показать чат
  beamwg logs                             журнал службы

Прочее:
  beamwg signal-server [--listen :8080] [--stun :3478]   свой сервер сигналинга
  beamwg version
`

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		os.Exit(ui.Main(nil))
	}
	if strings.Contains(args[0], "://") {
		os.Exit(ui.Main(args))
	}
	cmd, rest := args[0], args[1:]
	var err error
	switch cmd {
	case "help", "-h", "--help", "/?":
		fmt.Printf(usage, version.Version)
		return
	case "version", "--version":
		fmt.Println(version.Product, version.Version)
		return
	case "ui":
		os.Exit(ui.Main(rest))
	case "daemon":
		err = runDaemon(rest)
	case "service":
		err = serviceCmd(rest)
	case "driver":
		err = driverCmd(rest)
	case "signal-server":
		err = signalServer(rest)
	default:
		err = cliCmd(cmd, rest)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "Ошибка:", err)
		os.Exit(1)
	}
}

func newDaemon(stateDir, logFile string, verbose bool) (*daemon.Daemon, error) {
	logs := logring.New(2000)
	if verbose || !daemon.IsService() {
		logs.SetOutput(os.Stderr)
	}
	if stateDir == "" {
		stateDir = daemon.DefaultStateDir()
	}
	if logFile == "" {
		logFile = filepath.Join(stateDir, "beamwg.log")
	}
	if err := logs.SetFile(logFile, 4<<20); err != nil {
		fmt.Fprintln(os.Stderr, "log file:", err)
	}
	return daemon.New(stateDir, logs)
}

func runDaemon(args []string) error {
	fs := flag.NewFlagSet("daemon", flag.ExitOnError)
	state := fs.String("state", "", "state directory")
	sock := fs.String("socket", "", "control socket / pipe")
	logFile := fs.String("log", "", "log file")
	fs.Parse(args)
	d, err := newDaemon(*state, *logFile, true)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return daemon.Serve(ctx, d, *sock)
}

func serviceCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("укажите run, install, uninstall, start или stop")
	}
	switch args[0] {
	case "run":
		d, err := newDaemon("", "", false)
		if err != nil {
			return err
		}
		if daemon.IsService() {
			return daemon.RunService(func(ctx context.Context) error { return daemon.Serve(ctx, d, "") })
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		return daemon.Serve(ctx, d, "")
	case "install":
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		return daemon.InstallService(exe)
	case "uninstall":
		return daemon.UninstallService()
	case "start":
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		return daemon.StartService(exe)
	case "stop":
		return daemon.StopService()
	}
	return fmt.Errorf("неизвестная команда %q", args[0])
}

func driverCmd(args []string) error {
	if len(args) == 0 {
		return errors.New("укажите install или uninstall")
	}
	switch args[0] {
	case "install":
		return daemon.InstallDriver()
	case "uninstall":
		return daemon.UninstallDriver()
	}
	return fmt.Errorf("неизвестная команда %q", args[0])
}

func signalServer(args []string) error {
	fs := flag.NewFlagSet("signal-server", flag.ExitOnError)
	listen := fs.String("listen", ":8080", "HTTP listen address")
	stunAddr := fs.String("stun", ":3478", "STUN listen address (empty to disable)")
	fs.Parse(args)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *stunAddr != "" {
		pc, err := net.ListenPacket("udp", *stunAddr)
		if err != nil {
			return err
		}
		go stun.Serve(ctx, pc)
		fmt.Println("STUN on", *stunAddr)
	}
	s := sigsrv.NewServer()
	go func() {
		t := time.NewTicker(time.Minute)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Cleanup()
			}
		}
	}()
	srv := &http.Server{Addr: *listen, Handler: s, ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		srv.Close()
	}()
	fmt.Println("signaling (ntfy protocol) on", *listen, "—", s)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// --- command line client ---------------------------------------------------

type cli struct {
	c   *api.Client
	ctx context.Context
}

func (c *cli) state() (daemon.StateView, error) {
	var st daemon.StateView
	err := c.c.Get(c.ctx, "/api/state", &st)
	return st, err
}

// resolve finds a network by id, id prefix, name or 1-based index.
func (c *cli) resolve(arg string) (engine.Status, error) {
	st, err := c.state()
	if err != nil {
		return engine.Status{}, err
	}
	var matches []engine.Status
	for i, n := range st.Networks {
		if n.ID == arg || strings.EqualFold(n.Name, arg) || fmt.Sprint(i+1) == arg {
			return n, nil
		}
		if len(arg) >= 3 && strings.HasPrefix(n.ID, strings.ToLower(arg)) {
			matches = append(matches, n)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	return engine.Status{}, fmt.Errorf("сеть %q не найдена", arg)
}

func (c *cli) member(n engine.Status, arg string) (engine.MemberStatus, error) {
	for _, m := range n.Members {
		if m.Key == arg || m.IP == arg || strings.EqualFold(m.Name, arg) {
			return m, nil
		}
	}
	return engine.MemberStatus{}, fmt.Errorf("участник %q не найден", arg)
}

func need(args []string, n int, what string) error {
	if len(args) < n {
		return fmt.Errorf("не хватает аргументов: %s", what)
	}
	return nil
}

func cliCmd(cmd string, args []string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	c := &cli{c: api.NewClient(""), ctx: ctx}
	switch cmd {
	case "status", "ls", "list":
		return c.status(args)
	case "create":
		fs := flag.NewFlagSet("create", flag.ExitOnError)
		subnet := fs.String("subnet", "", "subnet, e.g. 10.144.5.0/24")
		port := fs.Int("port", 0, "UDP port (default: random)")
		name, flags := splitArgs(args)
		fs.Parse(flags)
		if name == "" {
			return errors.New("укажите имя сети")
		}
		var st engine.Status
		if err := c.c.Post(ctx, "/api/networks", map[string]any{"name": name, "subnet": *subnet, "port": *port}, &st); err != nil {
			return err
		}
		fmt.Printf("Сеть «%s» создана: id %s, подсеть %s, ваш адрес %s, порт %d\n", st.Name, st.ID, st.Prefix, st.Address, st.Port)
		return nil
	case "join":
		if err := need(args, 1, "ссылка"); err != nil {
			return err
		}
		var r struct{ ID string }
		if err := c.c.Post(ctx, "/api/join", map[string]string{"link": args[0]}, &r); err != nil {
			return err
		}
		fmt.Println("Подключаемся к сети", r.ID, "— состояние: beamwg status")
		return nil
	case "invite":
		if err := need(args, 1, "сеть"); err != nil {
			return err
		}
		n, err := c.resolve(args[0])
		if err != nil {
			return err
		}
		var r struct{ Link string }
		if err := c.c.Get(ctx, "/api/networks/"+n.ID+"/invite", &r); err != nil {
			return err
		}
		fmt.Println(r.Link)
		return nil
	case "phone":
		return c.phone(args)
	case "up", "connect", "down", "disconnect":
		if err := need(args, 1, "сеть"); err != nil {
			return err
		}
		n, err := c.resolve(args[0])
		if err != nil {
			return err
		}
		action := "connect"
		if cmd == "down" || cmd == "disconnect" {
			action = "disconnect"
		}
		return c.c.Post(ctx, "/api/networks/"+n.ID+"/"+action, nil, nil)
	case "leave", "delete", "rm":
		if err := need(args, 1, "сеть"); err != nil {
			return err
		}
		n, err := c.resolve(args[0])
		if err != nil {
			return err
		}
		return c.c.Do(ctx, http.MethodDelete, "/api/networks/"+n.ID, nil, nil)
	case "kick":
		pos, flags := splitAll(args)
		if err := need(pos, 2, "сеть и участник"); err != nil {
			return err
		}
		n, err := c.resolve(pos[0])
		if err != nil {
			return err
		}
		m, err := c.member(n, pos[1])
		if err != nil {
			return err
		}
		q := ""
		if contains(flags, "--ban") {
			q = "?ban=1"
		}
		return c.c.Do(ctx, http.MethodDelete, "/api/networks/"+n.ID+"/members/"+api.PathEscape(m.Key)+q, nil, nil)
	case "approve", "reject":
		if err := need(args, 2, "сеть и ключ"); err != nil {
			return err
		}
		n, err := c.resolve(args[0])
		if err != nil {
			return err
		}
		key := args[1]
		for _, p := range n.Pending {
			if strings.EqualFold(p.Name, key) {
				key = p.Key
			}
		}
		return c.c.Post(ctx, "/api/networks/"+n.ID+"/pending/"+api.PathEscape(key)+"/"+cmd, nil, nil)
	case "set":
		return c.set(args)
	case "config":
		return c.config(args)
	case "profile":
		if err := need(args, 1, "имя"); err != nil {
			return err
		}
		name := strings.Join(args, " ")
		return c.c.Post(ctx, "/api/settings", map[string]any{"profile": name}, nil)
	case "chat":
		return c.chat(args)
	case "logs":
		var r struct{ Lines []string }
		if err := c.c.Get(ctx, "/api/logs", &r); err != nil {
			return err
		}
		for _, l := range r.Lines {
			fmt.Println(l)
		}
		return nil
	}
	return fmt.Errorf("неизвестная команда %q (beamwg help)", cmd)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// splitArgs returns the first positional argument (joined if several words
// precede the flags) and the flags.
func splitArgs(args []string) (string, []string) {
	var pos []string
	for i, a := range args {
		if strings.HasPrefix(a, "-") {
			return strings.Join(pos, " "), args[i:]
		}
		pos = append(pos, a)
	}
	return strings.Join(pos, " "), nil
}

func splitAll(args []string) (pos, flags []string) {
	for _, a := range args {
		if strings.HasPrefix(a, "--") {
			flags = append(flags, a)
		} else {
			pos = append(pos, a)
		}
	}
	return
}

var stateNames = map[string]string{
	engine.StateStarting:   "запуск",
	engine.StateJoining:    "подключение к создателю сети",
	engine.StateWaiting:    "ожидает одобрения создателя",
	engine.StateConnecting: "соединение",
	engine.StateOnline:     "в сети",
	engine.StateError:      "ошибка",
	engine.StateStopped:    "отключена",
}

var pathNames = map[string]string{
	engine.PathSelf:    "это вы",
	engine.PathDirect:  "напрямую (P2P)",
	engine.PathRelay:   "через создателя сети",
	engine.PathOffline: "не в сети",
}

func (c *cli) status(args []string) error {
	st, err := c.state()
	if err != nil {
		return err
	}
	if contains(args, "--json") {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(st)
	}
	fmt.Printf("Компьютер: %s   (BeamWG %s, %s)\n", st.Settings.Profile, st.Version, st.OS)
	if len(st.Networks) == 0 {
		fmt.Println("Сетей нет. Создайте: beamwg create <имя>, или присоединитесь: beamwg join <ссылка>")
		return nil
	}
	for i, n := range st.Networks {
		role := "участник"
		if n.Role == engine.RoleHub {
			role = "создатель"
		}
		fmt.Printf("\n%d. «%s» [%s] — %s, %s", i+1, n.Name, n.ID, role, stateNames[n.State])
		if n.Error != "" {
			fmt.Printf(": %s", n.Error)
		}
		fmt.Println()
		if n.Prefix != "" {
			fmt.Printf("   Подсеть %s, адрес %s, UDP-порт %d, NAT: %s\n", n.Prefix, n.Address, n.Port, n.NAT)
		}
		if n.Role == engine.RoleHub && n.PublicEndpoint != "" {
			fmt.Printf("   Адрес для телефонов: %s (%s)\n", n.PublicEndpoint, n.EndpointSource)
			if n.EndpointWarning != "" {
				fmt.Printf("   ! %s\n", n.EndpointWarning)
			}
		}
		for _, p := range n.Pending {
			fmt.Printf("   ? заявка на вход: %s (%s) — beamwg approve %s %s\n", p.Name, p.OS, n.ID, p.Key)
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		for _, m := range n.Members {
			icon := "ПК"
			if m.Kind == engine.KindPhone {
				icon = "Тел"
			}
			if m.Hub {
				icon += "★"
			}
			rtt := ""
			if m.RTTMs > 0 {
				rtt = fmt.Sprintf("%.1f мс", m.RTTMs)
			}
			fmt.Fprintf(tw, "   %s\t%s\t%s\t%s\t%s\t%s\n", icon, m.IP, m.Name, pathNames[m.Path], rtt, m.Endpoint)
		}
		tw.Flush()
	}
	return nil
}

func (c *cli) phone(args []string) error {
	pos, flags := splitAll(args)
	if err := need(pos, 2, "add|show и сеть"); err != nil {
		return err
	}
	n, err := c.resolve(pos[1])
	if err != nil {
		return err
	}
	var pc engine.PhoneConfig
	switch pos[0] {
	case "add":
		name := strings.Join(pos[2:], " ")
		if name == "" {
			name = "Телефон"
		}
		if err := c.c.Post(c.ctx, "/api/networks/"+n.ID+"/phones", map[string]string{"name": name}, &pc); err != nil {
			return err
		}
	case "show":
		if err := need(pos, 3, "ключ или IP телефона"); err != nil {
			return err
		}
		m, err := c.member(n, pos[2])
		if err != nil {
			return err
		}
		if err := c.c.Get(c.ctx, "/api/networks/"+n.ID+"/phones/"+api.PathEscape(m.Key), &pc); err != nil {
			return err
		}
	default:
		return fmt.Errorf("неизвестная команда phone %q", pos[0])
	}
	for _, f := range flags {
		k, v, _ := strings.Cut(f, "=")
		switch k {
		case "--png":
			if err := os.WriteFile(v, pc.QR, 0o600); err != nil {
				return err
			}
		case "--conf":
			if err := os.WriteFile(v, []byte(pc.Config), 0o600); err != nil {
				return err
			}
		}
	}
	fmt.Printf("Телефон «%s», адрес %s, сервер %s (%s)\n", pc.Name, pc.IP, pc.Endpoint, pc.Source)
	if pc.Warning != "" {
		fmt.Println("!", pc.Warning)
	}
	fmt.Println("\nОтсканируйте QR-код в приложении AmneziaWG (+ → Сканировать QR-код):")
	if q, err := engine.QRText(pc.Config); err == nil {
		fmt.Println(q)
	}
	fmt.Println(pc.Config)
	return nil
}

func (c *cli) set(args []string) error {
	if err := need(args, 2, "сеть и key=value"); err != nil {
		return err
	}
	n, err := c.resolve(args[0])
	if err != nil {
		return err
	}
	var s engine.Settings
	for _, kv := range args[1:] {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("ожидается key=value: %q", kv)
		}
		b := v == "1" || v == "on" || v == "true" || v == "yes"
		switch k {
		case "name":
			s.Name = &v
		case "relay":
			s.Relay = &b
		case "approval":
			s.RequireApproval = &b
		case "endpoint":
			s.EndpointOverride = &v
		case "upnp":
			s.PortMapping = &b
		case "autoconnect":
			s.Enabled = &b
		default:
			return fmt.Errorf("неизвестный параметр %q", k)
		}
	}
	return c.c.Do(c.ctx, http.MethodPatch, "/api/networks/"+n.ID, s, nil)
}

// config changes global settings: stun=, signal=, gamemode=, private=,
// keep_running=.
func (c *cli) config(args []string) error {
	if len(args) == 0 {
		st, err := c.state()
		if err != nil {
			return err
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(st.Settings)
	}
	var p daemon.SettingsPatch
	for _, kv := range args {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return fmt.Errorf("ожидается key=value: %q", kv)
		}
		b := v == "1" || v == "on" || v == "true" || v == "yes"
		switch k {
		case "stun":
			list := []string{}
			if v != "" {
				list = strings.Split(v, ",")
			}
			p.STUN = &list
		case "signal":
			p.Signal = &v
		case "gamemode":
			p.GameMode = &b
		case "private":
			p.PrivateProfile = &b
		case "keep_running":
			p.KeepRunning = &b
		case "profile":
			p.Profile = &v
		default:
			return fmt.Errorf("неизвестный параметр %q", k)
		}
	}
	return c.c.Post(c.ctx, "/api/settings", p, nil)
}

func (c *cli) chat(args []string) error {
	if err := need(args, 1, "сеть"); err != nil {
		return err
	}
	n, err := c.resolve(args[0])
	if err != nil {
		return err
	}
	if len(args) > 1 {
		var m map[string]any
		return c.c.Post(c.ctx, "/api/networks/"+n.ID+"/chat", map[string]string{"text": strings.Join(args[1:], " ")}, &m)
	}
	var r struct {
		Messages []struct {
			Name, IP, Text string
			TS             int64
		}
	}
	if err := c.c.Get(c.ctx, "/api/networks/"+n.ID+"/chat", &r); err != nil {
		return err
	}
	for _, m := range r.Messages {
		fmt.Printf("[%s] %s (%s): %s\n", time.UnixMilli(m.TS).Format("15:04:05"), m.Name, m.IP, m.Text)
	}
	return nil
}
