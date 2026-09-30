//go:build windows

package ui

import (
	_ "embed"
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
)

// shell is the native Windows front end: a tray icon and a WebView2 window
// that is created on demand and destroyed when closed (the service keeps
// running; the UI process stays in the tray).
type shell struct {
	mu       sync.Mutex
	win      webview2.WebView
	opening  bool
	url      string
	quitOnce sync.Once
}

func newShell() *shell { return &shell{} }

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
	}
}

func (s *shell) run(u string, opts Options, onExit func()) int {
	setDPIAware()
	enableAutostartOnFirstRun()
	s.url = u
	if !opts.Hidden {
		s.show(u)
	}
	runtime.LockOSThread()
	systray.Run(s.onReady, nil)
	s.closeWindow()
	onExit()
	return 0
}

func (s *shell) onReady() {
	systray.SetIcon(trayIcon)
	systray.SetTitle("BeamWG")
	systray.SetTooltip("BeamWG VPN")
	systray.SetOnTapped(func() { s.show(s.url) })
	open := systray.AddMenuItem("Открыть BeamWG", "Показать окно")
	systray.AddSeparator()
	quit := systray.AddMenuItem("Выход", "Отключить сети и закрыть BeamWG")
	go func() {
		for {
			select {
			case <-open.ClickedCh:
				s.show(s.url)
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

func (s *shell) show(u string) {
	s.mu.Lock()
	if s.win != nil {
		w := s.win
		s.mu.Unlock()
		w.Dispatch(func() { bringToFront(uintptr(w.Window())) })
		return
	}
	if s.opening {
		s.mu.Unlock()
		return
	}
	s.opening = true
	s.mu.Unlock()
	go s.windowLoop(u)
}

func dataDir() string {
	base := os.Getenv("LOCALAPPDATA")
	if base == "" {
		base = os.TempDir()
	}
	return filepath.Join(base, "BeamWG", "WebView2")
}

func (s *shell) windowLoop(u string) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	w := webview2.NewWithOptions(webview2.WebViewOptions{
		AutoFocus: true,
		DataPath:  dataDir(),
		WindowOptions: webview2.WindowOptions{
			Title:  "BeamWG",
			Width:  1180,
			Height: 760,
			IconId: 1,
			Center: true,
		},
	})
	if w == nil {
		// The WebView2 runtime is missing: fall back to the browser.
		s.mu.Lock()
		s.opening = false
		s.mu.Unlock()
		_ = openURL(u)
		return
	}
	w.SetSize(880, 560, webview2.HintMin)
	s.mu.Lock()
	s.win, s.opening = w, false
	s.mu.Unlock()
	w.Navigate(u)
	w.Run()
	s.mu.Lock()
	s.win = nil
	s.mu.Unlock()
	w.Destroy()
}

func (s *shell) closeWindow() {
	s.mu.Lock()
	w := s.win
	s.mu.Unlock()
	if w != nil {
		w.Dispatch(func() { w.Terminate() })
	}
}

func (s *shell) quit() {
	s.quitOnce.Do(func() {
		s.closeWindow()
		systray.Quit()
	})
}
