; BeamWG VPN installer (NSIS 3).
;
; Built by scripts/build-windows.sh:
;   makensis -DVERSION=1.2.3 -DVERSION_4=1.2.3.0 -DDIST=/abs/path/dist installer.nsi
;
; The installer runs elevated and
;   * installs beamwg.exe (GUI + service), beamwg-cli.exe and wintun.dll for
;     the native architecture (x64 or ARM64),
;   * installs the Wintun driver silently,
;   * registers and starts the "BeamWG" Windows service (which also adds its
;     Windows Firewall rule),
;   * registers the beamwg:// (and myvpn://) URL schemes for invitations,
;   * installs the WebView2 runtime if it is missing (when bundled).
;
; Autostart of the tray application is per user and is switched on by the
; application itself on first launch (Settings → "Start with Windows").

Unicode true
ManifestDPIAware true
!include "MUI2.nsh"
!include "x64.nsh"
!include "LogicLib.nsh"
!include "FileFunc.nsh"
!include "WinVer.nsh"

!ifndef VERSION
  !define VERSION "0.1.0"
!endif
!ifndef VERSION_4
  !define VERSION_4 "0.1.0.0"
!endif
!ifndef DIST
  !define DIST "..\..\dist"
!endif

!define APP "BeamWG"
!define UNINST_KEY "Software\Microsoft\Windows\CurrentVersion\Uninstall\BeamWG"
!define RUN_KEY "Software\Microsoft\Windows\CurrentVersion\Run"
!define WEBVIEW2_GUID "{F3017226-FE2A-4295-8BDF-00C3A9A7E4C5}"

Name "BeamWG VPN"
OutFile "${DIST}\BeamWG-Setup-${VERSION}.exe"
InstallDir "$PROGRAMFILES64\BeamWG"
InstallDirRegKey HKLM "Software\BeamWG" "InstallDir"
RequestExecutionLevel admin
SetCompressor /SOLID lzma
BrandingText "BeamWG ${VERSION}"
ShowInstDetails show

VIProductVersion "${VERSION_4}"
VIAddVersionKey /LANG=0 "ProductName" "BeamWG VPN"
VIAddVersionKey /LANG=0 "FileDescription" "BeamWG VPN Setup"
VIAddVersionKey /LANG=0 "FileVersion" "${VERSION}"
VIAddVersionKey /LANG=0 "ProductVersion" "${VERSION}"
VIAddVersionKey /LANG=0 "LegalCopyright" "BeamWG contributors"

!define MUI_ICON "beamwg.ico"
!define MUI_UNICON "beamwg.ico"
!define MUI_ABORTWARNING
!define MUI_COMPONENTSPAGE_NODESC
!define MUI_FINISHPAGE_RUN
!define MUI_FINISHPAGE_RUN_TEXT "Запустить BeamWG"
!define MUI_FINISHPAGE_RUN_FUNCTION LaunchApp

!insertmacro MUI_PAGE_WELCOME
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_COMPONENTS
!insertmacro MUI_PAGE_INSTFILES
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "Russian"
!insertmacro MUI_LANGUAGE "English"

Function .onInit
  ${IfNot} ${RunningX64}
    MessageBox MB_ICONSTOP "BeamWG требует 64-разрядную Windows 10 или новее." /SD IDOK
    Abort
  ${EndIf}
  ${IfNot} ${AtLeastWin10}
    MessageBox MB_ICONSTOP "BeamWG требует Windows 10 или новее." /SD IDOK
    Abort
  ${EndIf}
  SetRegView 64
  SetShellVarContext all
FunctionEnd

Function un.onInit
  SetRegView 64
  SetShellVarContext all
FunctionEnd

; Start the UI without administrator rights (through Explorer).
Function LaunchApp
  Exec '"$WINDIR\explorer.exe" "$INSTDIR\beamwg.exe"'
FunctionEnd

!macro RegisterScheme SCHEME
  WriteRegStr HKLM "Software\Classes\${SCHEME}" "" "URL:BeamWG invitation"
  WriteRegStr HKLM "Software\Classes\${SCHEME}" "URL Protocol" ""
  WriteRegStr HKLM "Software\Classes\${SCHEME}\DefaultIcon" "" '"$INSTDIR\beamwg.exe",0'
  WriteRegStr HKLM "Software\Classes\${SCHEME}\shell\open\command" "" '"$INSTDIR\beamwg.exe" "%1"'
!macroend

; Stops the service and every running BeamWG process (upgrade / uninstall).
!macro StopBeamWG
  ${If} ${FileExists} "$INSTDIR\beamwg-cli.exe"
    DetailPrint "Остановка службы BeamWG…"
    nsExec::ExecToLog '"$INSTDIR\beamwg-cli.exe" service stop'
    Pop $0
  ${EndIf}
  nsExec::ExecToLog 'taskkill /IM beamwg.exe /F'
  Pop $0
  nsExec::ExecToLog 'taskkill /IM beamwg-cli.exe /F'
  Pop $0
  Sleep 800
!macroend

Function EnsureWebView2
  ReadRegStr $0 HKLM "SOFTWARE\WOW6432Node\Microsoft\EdgeUpdate\Clients\${WEBVIEW2_GUID}" "pv"
  ${If} $0 == ""
    ReadRegStr $0 HKLM "SOFTWARE\Microsoft\EdgeUpdate\Clients\${WEBVIEW2_GUID}" "pv"
  ${EndIf}
  ${If} $0 == ""
  ${OrIf} $0 == "0.0.0.0"
!ifdef WEBVIEW2_BOOTSTRAPPER
    DetailPrint "Установка Microsoft Edge WebView2 Runtime…"
    InitPluginsDir
    File "/oname=$PLUGINSDIR\MicrosoftEdgeWebview2Setup.exe" "${WEBVIEW2_BOOTSTRAPPER}"
    nsExec::ExecToLog '"$PLUGINSDIR\MicrosoftEdgeWebview2Setup.exe" /silent /install'
    Pop $0
!else
    DetailPrint "WebView2 Runtime не найден: окно BeamWG откроется в браузере."
!endif
  ${EndIf}
FunctionEnd

Section "BeamWG VPN" SecMain
  SectionIn RO
  SetOutPath "$INSTDIR"
  !insertmacro StopBeamWG

  ${If} ${IsNativeARM64}
    File "/oname=beamwg.exe" "${DIST}\windows-arm64\beamwg.exe"
    File "/oname=beamwg-cli.exe" "${DIST}\windows-arm64\beamwg-cli.exe"
    File "/oname=wintun.dll" "${DIST}\windows-arm64\wintun.dll"
  ${Else}
    File "/oname=beamwg.exe" "${DIST}\windows-amd64\beamwg.exe"
    File "/oname=beamwg-cli.exe" "${DIST}\windows-amd64\beamwg-cli.exe"
    File "/oname=wintun.dll" "${DIST}\windows-amd64\wintun.dll"
  ${EndIf}
  File "beamwg.ico"
  File "/oname=wintun-LICENSE.txt" "${DIST}\wintun-LICENSE.txt"

  DetailPrint "Установка драйвера Wintun…"
  nsExec::ExecToLog '"$INSTDIR\beamwg-cli.exe" driver install'
  Pop $0
  ${If} $0 != 0
    DetailPrint "Драйвер будет установлен при первом подключении сети (код $0)."
  ${EndIf}

  ; Registers the service (it runs beamwg.exe), adds the firewall rule for
  ; it and starts it.
  DetailPrint "Регистрация службы BeamWG…"
  nsExec::ExecToLog '"$INSTDIR\beamwg-cli.exe" service install'
  Pop $0
  ${If} $0 != 0
    MessageBox MB_ICONEXCLAMATION "Не удалось зарегистрировать службу BeamWG (код $0). Подробности — в журнале установки." /SD IDOK
  ${EndIf}

  ; beamwg:// (and myvpn://) invitation links open in the application.
  !insertmacro RegisterScheme "beamwg"
  !insertmacro RegisterScheme "myvpn"

  CreateShortcut "$SMPROGRAMS\BeamWG.lnk" "$INSTDIR\beamwg.exe" "" "$INSTDIR\beamwg.ico"

  Call EnsureWebView2

  WriteUninstaller "$INSTDIR\uninstall.exe"
  WriteRegStr HKLM "Software\BeamWG" "InstallDir" "$INSTDIR"
  WriteRegStr HKLM "${UNINST_KEY}" "DisplayName" "BeamWG VPN"
  WriteRegStr HKLM "${UNINST_KEY}" "DisplayVersion" "${VERSION}"
  WriteRegStr HKLM "${UNINST_KEY}" "Publisher" "BeamWG"
  WriteRegStr HKLM "${UNINST_KEY}" "DisplayIcon" "$INSTDIR\beamwg.exe"
  WriteRegStr HKLM "${UNINST_KEY}" "InstallLocation" "$INSTDIR"
  WriteRegStr HKLM "${UNINST_KEY}" "UninstallString" '"$INSTDIR\uninstall.exe"'
  WriteRegStr HKLM "${UNINST_KEY}" "QuietUninstallString" '"$INSTDIR\uninstall.exe" /S'
  WriteRegDWORD HKLM "${UNINST_KEY}" "NoModify" 1
  WriteRegDWORD HKLM "${UNINST_KEY}" "NoRepair" 1
  ${GetSize} "$INSTDIR" "/S=0K" $0 $1 $2
  IntFmt $0 "0x%08X" $0
  WriteRegDWORD HKLM "${UNINST_KEY}" "EstimatedSize" "$0"
SectionEnd

Section "Ярлык на рабочем столе" SecDesktop
  CreateShortcut "$DESKTOP\BeamWG.lnk" "$INSTDIR\beamwg.exe" "" "$INSTDIR\beamwg.ico"
SectionEnd

Section "Uninstall"
  DetailPrint "Отключение сетей и удаление службы…"
  ; Stopping the service disconnects the networks, removes the virtual
  ; adapters and releases the ports opened on the router.
  nsExec::ExecToLog '"$INSTDIR\beamwg-cli.exe" service uninstall'
  Pop $0
  nsExec::ExecToLog 'taskkill /IM beamwg.exe /F'
  Pop $0
  nsExec::ExecToLog 'taskkill /IM beamwg-cli.exe /F'
  Pop $0
  Sleep 800
  ; Removes the Wintun driver unless another application still has adapters.
  nsExec::ExecToLog '"$INSTDIR\beamwg-cli.exe" driver uninstall'
  Pop $0

  ; The service removes its firewall rules when uninstalled; this is a
  ; fallback for a broken installation.
  nsExec::ExecToLog 'netsh advfirewall firewall delete rule name="BeamWG"'
  Pop $0
  nsExec::ExecToLog `powershell.exe -NoProfile -NonInteractive -ExecutionPolicy Bypass -Command "Remove-NetFirewallRule -DisplayName 'BeamWG*' -ErrorAction SilentlyContinue"`
  Pop $0
  DeleteRegKey HKLM "Software\Classes\beamwg"
  ReadRegStr $0 HKLM "Software\Classes\myvpn\shell\open\command" ""
  ${If} $0 == '"$INSTDIR\beamwg.exe" "%1"'
    DeleteRegKey HKLM "Software\Classes\myvpn"
  ${EndIf}
  DeleteRegValue HKLM "${RUN_KEY}" "BeamWG"
  DeleteRegValue HKCU "${RUN_KEY}" "BeamWG"
  DeleteRegKey HKCU "Software\BeamWG"
  DeleteRegKey HKLM "${UNINST_KEY}"
  DeleteRegKey HKLM "Software\BeamWG"

  Delete "$SMPROGRAMS\BeamWG.lnk"
  Delete "$DESKTOP\BeamWG.lnk"
  Delete "$INSTDIR\beamwg.exe"
  Delete "$INSTDIR\beamwg-cli.exe"
  Delete "$INSTDIR\wintun.dll"
  Delete "$INSTDIR\wintun-LICENSE.txt"
  Delete "$INSTDIR\beamwg.ico"
  Delete "$INSTDIR\uninstall.exe"
  RMDir "$INSTDIR"

  MessageBox MB_YESNO|MB_ICONQUESTION "Удалить также сети, ключи и настройки BeamWG ($APPDATA\BeamWG)?$\r$\nБез них созданные вами сети нельзя будет восстановить." /SD IDNO IDNO keep
    RMDir /r "$APPDATA\BeamWG"
  keep:
SectionEnd
