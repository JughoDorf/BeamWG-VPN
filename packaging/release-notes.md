## BeamWG {{VERSION}} — виртуальная локальная сеть на AmneziaWG

### Windows 10 / 11
Скачайте **`BeamWG-Setup-{{VERSION}}.exe`** (в списке файлов ниже) и запустите.
Установщик сам поставит драйвер Wintun, службу BeamWG и, если нужно, Microsoft
Edge WebView2.

Установщик не подписан цифровой подписью: если Windows SmartScreen предупредит
о неизвестном издателе, нажмите «Подробнее» → «Выполнить в любом случае».

Переносная версия без установки: `BeamWG-{{VERSION}}-windows-amd64.zip`
(для ARM64 — `…-windows-arm64.zip`). Распакуйте, запустите `beamwg.exe` и
нажмите «Запустить службу».

### Телефон
Установите приложение **AmneziaWG** (Google Play, App Store), на компьютере
создателя сети нажмите «Подключить телефон» и отсканируйте QR-код.

### Linux
`BeamWG-{{VERSION}}-linux-amd64.tar.gz` (и `arm64`) — программа и unit-файл
systemd.

Контрольные суммы файлов — в `SHA256SUMS.txt`.
Подробная инструкция: [README](https://github.com/{{REPO}}/blob/{{TAG}}/README.md).
