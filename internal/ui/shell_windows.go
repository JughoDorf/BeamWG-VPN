//go:build windows

package ui

import (
	_ "embed"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"sync"

	"fyne.io/systray"
	webview2 "github.com/jchv/go-webview2"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

//go:embed assets/beamwg.ico
var trayIcon []byte

var (
	user32                            = windows.NewLazySystemDLL("user32.dll")
	procSetProcessDpiAwarenessContext = user32.NewProc("SetProcessDpiAwarenessContext")
	procSetProcessDPIAware            = user32.NewProc("SetProcessDPIAware")
	procShowWindow                    = user32.NewProc("ShowWindow")
	procSetForegroundWindow           = user32.NewProc("SetForegroundWindow")
	procAllowSetForegroundWindow      = user32.NewProc("AllowSetForegroundWindow")
	procGetDpiForSystem               = user32.NewProc("GetDpiForSystem")
)

// shell is the native Windows front end: a tray icon and small fixed-size
// WebView2 windows (main list, chat per network, settings) created on
// demand and destroyed when closed. The service keeps running; the UI
// process stays in the tray.
type shell struct {
	mu       sync.Mutex
	wins     map[string]*nativeWindow
	base     string // UI address with the access secret
	quitOnce sync.Once
}

type nativeWindow struct {
	w       webview2.WebView // nil while opening
	pending string           // URL to show once the window exists
}

// windowSpec is the size (in 96-DPI pixels) and title of each kind of window.
type windowSpec struct {
	title string
	w, h  int
}

var windowSpecs = map[string]windowSpec{
	"main":     {"BeamWG", 400, 640},
	"chat":     {"Чат — BeamWG", 440, 600},
	"settings": {"Настройки — BeamWG", 520, 640},
}

func newShell() *shell { return &shell{wins: map[string]*nativeWindow{}} }

func setDPIAware() {
	// DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = -4
	if procSetProcessDpiAwarenessContext.Find() == nil {
		if r, _, _ := procSetProcessDpiAwarenessContext.Call(uintptr(^uintptr(3))); r != 0 {
			return
		}
	}
	if procSetProcessDPIAware.Find() == nil {
		procSetProcessDPIAware.Call()
	}
}

func openURL(u string) error {
	return windows.ShellExecute(0, windows.StringToUTF16Ptr("open"), windows.StringToUTF16Ptr(u), nil, nil, windows.SW_SHOWNORMAL)
}

func exePath() string {
	p, err := os.Executable()
	if err != nil {
		return "beamwg.exe"
	}
	return p
}

// startServiceElevated asks for administrator rights (UAC) and starts the
// BeamWG service.
func startServiceElevated() error {
	return windows.ShellExecute(0, windows.StringToUTF16Ptr("runas"), windows.StringToUTF16Ptr(exePath()),
		windows.StringToUTF16Ptr("service start"), nil, windows.SW_HIDE)
}

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

func autostartEnabled() (bool, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		return false, nil
	}
	defer k.Close()
	_, _, err = k.GetStringValue("BeamWG")
	return err == nil, nil
}

func setAutostart(on bool) error {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !on {
		if err := k.DeleteValue("BeamWG"); err != nil && err != registry.ErrNotExist {
			return err
		}
		return nil
	}
	return k.SetStringValue("BeamWG", `"`+exePath()+`" --hidden`)
}

// enableAutostartOnFirstRun turns autostart on the first time a user opens
// BeamWG (the tray icon is how people reach their networks and how paused
// networks come back after a reboot). Turning it off in the settings sticks.
func enableAutostartOnFirstRun() {
	k, _, err := registry.CreateKey(registry.CURRENT_USER, `Software\BeamWG`, registry.QUERY_VALUE|registry.SET_VALUE)
	if err != nil {
		return
	}
	defer k.Close()
	if _, _, err := k.GetIntegerValue("AutostartInitialized"); err == nil {
		return
	}
	if setAutostart(true) == nil {
		_ = k.SetDWordValue("AutostartInitialized", 1)
	}
}

func (s *shell) hooks() Hooks {
	return Hooks{
		PlatformNative: true,
		Quit:           s.quit,
		StartService:   startServiceElevated,
		Autostart:      autostartEnabled,
		SetAutostart:   setAutostart,
		OpenURL:        openURL,
		OpenWindow:     s.openWindow,
	}
}

func (s *shell) run(u string, opts Options, onExit func()) int {
	setDPIAware()
	enableAutostartOnFirstRun()
	s.base = u
	if !opts.Hidden {
		s.show(u)
	}
	runtime.LockOSThread()
	systray.Run(s.onReady, nil)
	s.closeWindows()
	onExit()
	return 0
}

func (s *shell) onReady() {
	systray.SetIcon(trayIcon)
	systray.SetTitle("BeamWG")
	systray.SetTooltip("BeamWG VPN")
	systray.SetOnTapped(func() { s.show(s.base) })
	open := systray.AddMenuItem("Открыть BeamWG", "Показать окно")
	systray.AddSeparator()
	quit := systray.AddMenuItem("Выход", "Отключить сети и закрыть BeamWG")
	go func() {
		for {
			select {
			case <-open.ClickedCh:
				s.show(s.base)
			case <-quit.ClickedCh:
				s.quit()
				return
			}
		}
	}()
}

func bringToFront(hwnd uintptr) {
	const swRestore = 9
	procShowWindow.Call(hwnd, swRestore)
	procSetForegroundWindow.Call(hwnd)
}

// beforeForward lets the running instance take the foreground when a
// second instance forwards an invitation link to it.
func beforeForward() {
	const asfwAny = ^uintptr(0)
	procAllowSetForegroundWindow.Call(asfwAny)
}

// show opens (or brings forward) the main window.
func (s *shell) show(u string) { s.open("main", "main", u) }

// openWindow opens a chat window for a network or the settings window.
func (s *shell) openWindow(view, network string) error {
	if _, ok := windowSpecs[view]; !ok || view == "main" {
		return fmt.Errorf("unknown window %q", view)
	}
	q := url.Values{"view": {view}}
	if network != "" {
		q.Set("net", network)
	}
	key := view
	if view == "chat" {
		key = "chat:" + network
	}
	s.open(key, view, s.base+"&"+q.Encode())
	return nil
}

func (s *shell) open(key, view, u string) {
	s.mu.Lock()
	if nw, ok := s.wins[key]; ok {
		w := nw.w
		if w == nil {
			nw.pending = u
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
		w.Dispatch(func() {
			if view != "main" {
				w.Navigate(u) // e.g. settings for another network
			}
			bringToFront(uintptr(w.Window()))
		})
		return
	}
	s.wins[key] = &nativeWindow{}
	s.mu.Unlock()
	go s.windowLoop(key, view, u)
}

// scale converts 96-DPI pixels to physical pixels (the process is
// per-monitor DPI aware, and go-webview2 sizes windows in pixels).
func scale(px int) int {
	if procGetDpiForSystem.Find() != nil {
		return px
	}
	dpi, _, _ := procGetDpiForSystem.Call()
	if dpi == 0 {
		return px
	}
	return px * int(dpi) / 96
}

func dataDir() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "BeamWG", "WebView2")
}

func (s *shell) windowLoop(key, view, u string) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	spec := windowSpecs[view]
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		AutoFocus: true,
		DataPath:  dataDir(),
		WindowOptions: webview2.WindowOptions{
			Title:  spec.title,
			Width:  uint(scale(spec.w)),
			Height: uint(scale(spec.h)),
			IconId: 1,
			Center: true,
		},
	})
	if w == nil {
		// The WebView2 runtime is missing: fall back to the browser.
		s.mu.Lock()
		delete(s.wins, key)
		s.mu.Unlock()
		_ = openURL(u)
		return
	}
	// Fixed size: no resizing and no maximize button.
	w.SetSize(scale(spec.w), scale(spec.h), webview2.HintFixed)
	s.mu.Lock()
	nw := s.wins[key]
	nw.w = w
	if nw.pending != "" {
		u, nw.pending = nw.pending, ""
	}
	s.mu.Unlock()
	w.Navigate(u)
	w.Run()
	s.mu.Lock()
	delete(s.wins, key)
	s.mu.Unlock()
	w.Destroy()
}

func (s *shell) closeWindows() {
	s.mu.Lock()
	var list []webview2.WebView
	for _, nw := range s.wins {
		if nw.w != nil {
			list = append(list, nw.w)
		}
	}
	s.mu.Unlock()
	for _, w := range list {
		w.Dispatch(w.Terminate)
	}
}

func (s *shell) quit() {
	s.quitOnce.Do(func() {
		s.closeWindows()
		systray.Quit()
	})
}
