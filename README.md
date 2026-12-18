# VM NS3 Lab

Стенд измеряет время HTTPS-загрузки и полезную скорость передачи файла 10 МиБ через модель ns-3. Клиент и сервер работают в разных внутренних сетях VirtualBox. Третья ВМ соединяет сети через модель и записывает трафик с двух сторон.

## Домашнее задание № 1

Команда vmlab-events анализирует JSONL-события о завершённых попытках. Она собирается и проверяется на одной ВМ с ALT и Go. Команды, схемы, контрольный набор и результаты измерений приведены в [материалах ДЗ1](homework/dz1/README.md).

## Подготовка

Целевая среда — Windows 11, VirtualBox 7.2, Wireshark с TShark 4.6.10, Go от 1.26 и WebView2 для окна. Для разбора RTT нужен Python 3. Понадобятся [три подготовленных шаблона ALT Server 11.1](stand/README.md) со снимками и доступом по ключу. Установка ОС и создание образов выполняются отдельно. Проверка проводилась на одном хосте.

В PowerShell из корня проекта выполните команды ниже. Здесь же создаётся каталог данных `projects/`.

```powershell
$env:VMLAB_VBOXMANAGE = "$env:ProgramFiles\Oracle\VirtualBox\VBoxManage.exe"
$env:VMLAB_TSHARK = "$env:ProgramFiles\Wireshark\tshark.exe"
$env:VMLAB_SSH_KEY = "$env:USERPROFILE\.ssh\vmlab_ed25519"
go test -count=1 -v ./...
go vet ./...
go build -o vmlab.exe ./cmd/vmlab
go build -tags production -ldflags '-H windowsgui' -o vmlab-gui.exe ./cmd/vmlab-gui
```

Создайте конфигурацию **один раз для нового проекта**. В примере указаны условные контрольные значения, которые потребуется заменить. Для каждой роли укажите имя шаблона, UUID выключенного снимка из `VBoxManage snapshot ИМЯ list` и отпечаток вида `SHA256:…` из консоли доверенного гостя (`ssh-keygen -E sha256 -lf /etc/ssh/ssh_host_ed25519_key.pub`). В `payload_sha256` запишите 64 строчные шестнадцатеричные цифры из `payload.sha256` на Server.

```powershell
$lab = Get-Content examples/lab.json -Raw | ConvertFrom-Json
$lab.name = 'vmlab-' + (Get-Date -Format 'yyMMdd-HHmmss')
$lab | ConvertTo-Json -Depth 8 | Set-Content lab-local.json -Encoding ascii
notepad.exe lab-local.json
```

Сохраните файл. При возобновлении работы используйте прежний файл и рабочий каталог. Для другой копии или нового снимка выберите свободное имя, чтобы имена клонов не пересекались в VirtualBox.

## Запуск

```powershell
$name = (Get-Content lab-local.json -Raw | ConvertFrom-Json).name
.\vmlab.exe validate --config lab-local.json --plan examples/control-a.json
.\vmlab.exe prepare --config lab-local.json
.\vmlab.exe inspect --project $name
.\vmlab.exe demo --project $name
.\vmlab.exe down --project $name
```

После каждой команды проверяйте `$LASTEXITCODE`. При ненулевом коде разберите причину перед продолжением. Для полной приёмки следуйте [порядку П1–П8](stand/README.md#приёмка) с самого начала.

`prepare` разворачивает три клона, ждёт SSH с проверкой ключей, собирает модель, сверяет ЦС и файл. Журнал находится в `projects/<имя>/prepare/prepare.log`. Команды `up` и `prepare` подбирают свободные порты при первом запуске и затем используют сохранённые значения. Фактические порты и UUID показывает `inspect`. Повторный `prepare` продолжает подготовку после прерывания.

`demo` фиксирует три плана из `examples/`, выполняет контроль, A и B с отдельным прогревом каждой серии. Успех означает 1/1, 2/2 и 2/2 зачётных повторов. Задержка в одну сторону составляет 0 мс для контроля и A, 25 мс для B. Профиль `validated-local-v1` допускает эти две задержки, 10 Мбит/с, потери 0%, один или два повтора, seed 100, тайм-аут 120 с и один поток выполнения.

В `projects/<имя>/` хранятся база `state.sqlite`, первичные данные `series/<серия>/runs/<run>/attempts/<attempt>/`, снимки `reports/<серия>/<снимок>/` и сравнения `reports/comparisons/<ID>/`. Откройте `report.html` и `compare.html` в браузере. Для переноса сохраните весь каталог проекта. Команда `down` выключает ВМ с сохранением дисков и результатов.

## Графическое приложение

```powershell
.\vmlab-gui.exe --root . --plans examples --config lab-local.json
```

В разделе «Стенд» выполните подготовку. В «Новом эксперименте» выберите демонстрацию или свои параметры. В «Истории» доступны остановка, возобновление, отчёты, PCAP и журналы. В «Сравнении» укажите снимки A и B. Выключите клоны в разделе «Стенд». Окно и CLI используют общую базу. Удаление доступно только через CLI.

Сборка использует готовый интерфейс из `frontend/dist`. После изменения TypeScript обновите его перед сборкой окна.

```powershell
go run github.com/evanw/esbuild/cmd/esbuild@v0.25.1 cmd/vmlab-gui/frontend/src/main.ts --bundle --target=es2020 --outfile=cmd/vmlab-gui/frontend/dist/main.js
```

## Технологии и автор

Go, Wails 2, TypeScript, VirtualBox, ns-3.44, nginx, curl, tcpdump, TShark, SQLite (`modernc.org/sqlite`), `golang.org/x/crypto/ssh`. Автор проекта — Д. А. Баранов, КЕ-23-02.
